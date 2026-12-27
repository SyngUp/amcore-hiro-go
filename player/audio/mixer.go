package audio

import (
	"math"
	"slices"
	"time"
)

// voices are the voices playing, or fading out, under mu.
var voices []*voice

// The output's clock, under mu: the frames mixed so far, how many of the
// latest the device holds, not heard yet, and how many it holds at most.
// When smoothClock is true (real OS audio output), mixAt and mixFrames
// interpolate Position smoothly between writes.
var (
	mixed       int64
	unheard     int64
	held        int64
	smoothClock bool
	mixAt       time.Time
	mixFrames   int64
	draining    bool // no write in progress: the device can play out its whole queue
)

// The most recently requested output, under mu. Remember its layout
// across pauses even when the open device could only accept stereo.
var (
	fixedMixRate int // system contexts with a single negotiated rate (Web Audio)
	wanted       = defaultRate
	wantedLayout = stereoLayout
)

// wantedRate returns the rate the output is to run at: the newest voice
// playing's, within the rates it opens at, or, with none playing, the one
// it was to run at before, so that a pause doesn't open it again. That is
// not always the rate it runs at: a device may have refused it. Under mu.
func wantedRate() int {
	r, _ := wantedFormat()
	return r
}

// wantedFormat returns the requested rate and speaker layout. Under mu.
func wantedFormat() (int, speakerLayout) {
	if fixedMixRate != 0 {
		return fixedMixRate, stereoLayout
	}
	if selected.rate > 0 {
		return selected.rate, stereoLayout
	}
	for i := len(voices) - 1; i >= 0; i-- {
		if v := voices[i]; v.playing && !v.closed {
			wanted, wantedLayout = v.outputRate(), v.outputLayout()
			break
		}
	}
	return wanted, wantedLayout
}

func writeFloorFor(voiceRate, speed float64) int {
	if outWriteFrames <= 0 || sampleRate <= 0 || voiceRate <= 0 || speed <= 0 {
		return 0
	}
	return int(math.Ceil(float64(outWriteFrames)*voiceRate*speed/float64(sampleRate))) + 3
}

func (v *voice) writeFloorLocked() int {
	return writeFloorFor(v.rate, v.speed)
}

func (v *voice) syncMinWriteLocked() {
	if s, ok := v.src.(*stream); ok {
		s.setMinWrite(v.writeFloorLocked())
	}
}

func syncStreamWriteFloorsLocked() {
	for _, v := range voices {
		v.syncMinWriteLocked()
		if v.link != nil && v.link.next != nil && v.link.next.v != nil {
			v.link.next.v.syncMinWriteLocked()
		}
	}
}

func setFormat(rate int, layout speakerLayout, writeFrames int) {
	mu.Lock()
	defer mu.Unlock()
	if !testMode {
		sampleRate, rampFrames = rate, max(rate/200, 1)
		outChannels, outLayout = layout.channels(), layout
		outWriteFrames = max(writeFrames, 0)
		syncStreamWriteFloorsLocked()
	}
}

func clearWriteFrames() {
	mu.Lock()
	defer mu.Unlock()
	if !testMode {
		outWriteFrames = 0
		syncStreamWriteFloorsLocked()
	}
}

// rewindHeard takes every voice back to where it was last heard, as the
// device dropped what it held of them: faded frames past the one heard as
// it began to, which were heard fading out, so that playing again neither
// plays those twice nor leaves any out. Those playing go on from there,
// fading in, and those that play no more leave the voices there, with
// nothing of them left to fade out, so that the output has nothing to
// stay open or open again for. Under no lock.
func rewindHeard(faded int64) {
	mu.Lock()
	defer mu.Unlock()
	// No further than what was mixed.
	last := min(heard()+faded, mixed)
	n := 0
	for _, v := range voices {
		if !v.closed && !v.seekable() {
			// Dropped hardware frames cannot be recovered from live radio.
			// Continue with the PCM still buffered in this voice and decoder.
			v.marks = v.marks[:0]
		} else if !v.closed && !v.cut {
			if t := v.link; t != nil && t.played > 0 {
				b := t.next.v
				pos := int64(b.position(b.posAt(last)))
				b.src.seek(pos)
				b.reset(pos)
				t.played = int64(math.Round(float64(pos) * float64(sampleRate) / (b.rate * b.speed)))
			}
			f := int64(v.position(v.posAt(last)))
			v.src.seek(f)
			v.reset(f)
		}
		if v.playing && !v.closed {
			v.snap, v.fadeIn = false, true
			v.fadePos, v.fadeFrames = 0, 0
			voices[n] = v
			n++
			continue
		}
		v.gain, v.target, v.rampLeft = [4]float32{}, [4]float32{}, 0
		v.fadeInDur, v.fadePos, v.fadeFrames = 0, 0, 0
		v.active = false
		if v.orphan {
			v.close()
		}
	}
	clear(voices[n:])
	voices = voices[:n]
	unheard = 0
	mixFrames = 0
	draining = false
}

// setHeld tells the mixer that a device opened which holds n frames ahead
// of what is heard, and none of what was mixed before.
func setHeld(n int64, smooth bool) {
	mu.Lock()
	defer mu.Unlock()
	if !testMode {
		held, unheard = n, 0
		smoothClock, mixFrames, draining = smooth, 0, false
	}
}

// changeHeld tells the mixer that the device open holds n frames ahead of
// what is heard, not as many as it was said to, of what was mixed so far.
func changeHeld(n int64) {
	mu.Lock()
	defer mu.Unlock()
	if testMode {
		return
	}
	if unheard >= held {
		// It was full: it holds n.
		unheard = n
	}
	held, unheard = n, min(unheard, n)
}

// heard returns the output's frame heard now: the frames mixed before it
// are.
func heard() int64 {
	h := mixed - unheard
	if smoothClock && (draining || unheard >= held) && held > 0 && mixFrames > 0 {
		elapsed := int64(time.Since(mixAt).Seconds() * float64(sampleRate))
		limit := mixFrames
		if draining {
			limit = unheard
		}
		h += min(max(elapsed, 0), limit)
	}
	return h
}

// A source gives a voice its frames. Its methods run under mu and never
// block.
type source interface {
	// read reads frames into dst, interleaved, and returns how many it
	// read: fewer than fit only at the end, where ended is true, or while
	// a stream decodes, where it is false. It goes on from the start when
	// looping.
	read(dst []float32) (n int, ended bool)
	seek(frame int64)
	// setLoop sets whether the source loops, from frame start to end
	// (0 for its end).
	setLoop(loop bool, start, end int64)
	close()
}

// A voice is a player's state: its source, where it is, and how it
// resamples to the output.
type voice struct {
	owner  *Output
	bits   int
	fx     *processing
	src    source
	rate   float64
	ch     int // source channel count: 1..MaxChannels
	layout speakerLayout
	length int64 // frames, or -1

	syncAt time.Time // intended presentation time of the first source frame

	playing bool // as the API sees it
	active  bool // in voices, which it stays in while fading out
	snap    bool // starts at its start: no fade in
	cut     bool // already repositioned; never rewind the new cursor on flush
	fadeIn  bool // resumes in the middle: fades in from silence
	closed  bool
	orphan  bool // its Player is gone: close at the end
	atEnd   bool // played to its end, for mix to tell the OnEnd listeners

	link, queued *Transition
	pinnedRate   int
	pinnedLayout speakerLayout

	onEnd   []endListener
	nextEnd uint64

	volume, pan, speed float64
	pitch              bool // preserves pitch at its speed: stretched by st
	loop               bool
	loopStart, loopEnd int64 // frames, loopEnd 0 for the end

	// The four source frames the output is interpolated between, the
	// second at idx, and how far the output is past it.
	hist  [4][MaxChannels]float32
	idx   int64
	phase float64
	end   int64 // the frame after the last, once the source ended, or -1

	in    []float32 // frames read from the source and not yet used
	inPos int
	inLen int

	// Time-stretches the source once its player preserved pitch, which
	// counts where hist is in the source: nil for every other voice.
	st *stretcher

	// The gains applied, a 2×2 matrix from the source's channels to the
	// output's (ll, rl, lr, rr), ramping to target.
	gain, target, step [4]float32
	rampLeft           int
	joinRamp           int // one-shot complementary rendition handoff

	// Sample-time cosine fade-in requested by PlayFadeIn: fadeInDur is
	// converted to fadeFrames at the active output sampleRate when mixing
	// starts, so open/prefill delays cannot freeze or skip the ramp.
	fadeInDur  time.Duration
	fadePos    int
	fadeFrames int

	// Where the voice was in its source as the output mixed its frames,
	// oldest first, for Position to say where it is heard.
	marks []mark
}

// A mark is the voice at output frame out: at frame pos of its source,
// counted on past its loop's end. Between two marks the voice moved
// evenly, or stood still where they are at the same pos.
type mark struct {
	out int64
	pos float64
}

// reset starts the voice over at frame f of its source, which the caller
// has moved there.
func (v *voice) reset(f int64) {
	v.syncAt = time.Time{}
	v.cut = false
	if v.fx != nil {
		v.fx.processor.Reset()
	}
	v.hist = [4][MaxChannels]float32{}
	// Three frames come in before the first output: the second is f.
	v.idx = f - 3
	v.phase = 3
	v.end = -1
	v.inPos, v.inLen = 0, 0
	if v.st != nil {
		v.st.reset(f, v.pitch)
	}
	// What it mixed before is not where it is any more, even while heard.
	v.marks = v.marks[:0]
}

// alignStart runs under mu once, before the first mix. Never seek a
// decoder here: another network round trip would invalidate the clock.
func (v *voice) alignStart(heard time.Time) {
	at := v.syncAt
	v.syncAt = time.Time{}
	if at.IsZero() || !heard.After(at) || v.loop || v.phase != 3 || v.speed != 1 {
		return
	}
	skip := int64(math.Round(heard.Sub(at).Seconds() * v.rate))
	pos := v.idx + 3
	if skip <= 0 || (v.length >= 0 && skip >= v.length-pos) {
		return
	}
	switch s := v.src.(type) {
	case *memSource:
		s.seek(pos + skip)
	case *stream:
		skip = s.skipBuffered(skip, v.writeFloorLocked())
		if skip <= 0 {
			return
		}
	default:
		return
	}
	v.reset(pos + skip)
}

// ended reports whether the voice played to the end of its source.
func (v *voice) ended() bool { return v.end >= 0 && v.idx >= v.end }

// at returns the source frame the voice mixes next, counted on past its
// loop's end.
func (v *voice) at() float64 {
	if st := v.st; st != nil {
		return st.tags[1] + v.phase*(st.tags[2]-st.tags[1])
	}
	return float64(v.idx) + v.phase
}

func (v *voice) mono() bool { return v.ch == 1 }

// stretch gives the voice a stretcher, which goes on from the frames it
// holds, as its player starts to preserve pitch.
func (v *voice) stretch() {
	ch := v.ch
	st := newStretcher(int(v.rate), ch)
	// The frame coming in next is at idx+3, and the second of hist at idx.
	st.reset(v.idx+3, true)
	for k := range st.tags {
		st.tags[k] = float64(v.idx - 1 + int64(k))
	}
	st.n = copy(st.buf, v.in[v.inPos:v.inLen]) / ch
	st.rd += int64(st.n)
	v.inPos = v.inLen
	v.st = st
}

// mark notes that the output mixes frame out with the voice where it is,
// and forgets the marks before the frame heard.
func (v *voice) mark(out, heard int64) {
	m := mark{out, v.at()}
	if n := len(v.marks); n > 0 && v.marks[n-1] == m {
		return
	}
	k := 0
	for k+1 < len(v.marks) && v.marks[k+1].out <= heard {
		k++
	}
	v.marks = append(v.marks[:copy(v.marks, v.marks[k:])], m)
}

// heardAt returns the source frame the voice was at when the output mixed
// what is heard now, counted on past its loop's end. Until the output plays
// what it mixed since a seek, that is where it seeked to.
func (v *voice) heardAt() float64 { return v.posAt(heard()) }

// posAt returns the source frame the voice was at when the output mixed
// its frame h, counted on past its loop's end, or where it is now for a
// frame it has no mark past.
func (v *voice) posAt(h int64) float64 {
	k := slices.IndexFunc(v.marks, func(m mark) bool { return m.out > h })
	switch k {
	case -1:
		return v.at()
	case 0:
		return v.marks[0].pos
	}
	a, b := v.marks[k-1], v.marks[k]
	return a.pos + (b.pos-a.pos)*float64(h-a.out)/float64(b.out-a.out)
}

// position returns source frame p, counted on past the loop's end, as a
// frame of the source.
func (v *voice) position(p float64) float64 {
	p = max(p, 0)
	if v.length == 0 {
		return 0
	}
	if v.loop {
		end := float64(v.loopEnd)
		if end <= 0 {
			end = float64(v.length)
		}
		if start := float64(v.loopStart); end > start && p >= end {
			p = start + math.Mod(p-start, end-start)
		}
		return p
	}
	if v.length > 0 {
		p = min(p, float64(v.length))
	}
	return p
}

func (v *voice) close() {
	if v.closed {
		return
	}
	if v.link != nil {
		v.link.cancel()
	}
	if v.queued != nil {
		v.queued.cancel()
	}
	v.closed = true
	v.playing = false
	v.src.close()
}

// next shifts in the source's next frame, and reports false while a stream
// has none decoded yet.
func (v *voice) next() bool {
	ch := v.ch
	if v.inPos >= v.inLen {
		if v.end >= 0 {
			// Past the end, silence.
			v.shiftZero()
			if v.st != nil {
				v.st.push(v.st.next)
			}
			return true
		}
		var n int
		var ended bool
		if v.st != nil {
			n, ended = v.readStretched()
		} else {
			if v.in == nil {
				v.in = make([]float32, 256*ch)
			}
			n, ended = v.src.read(v.in)
		}
		v.inPos, v.inLen = 0, n*ch
		if n == 0 {
			if !ended {
				return false
			}
			// The frame coming in would be at idx+3.
			v.end = v.idx + 3
			v.shiftZero()
			if v.st != nil {
				v.st.push(v.st.next)
			}
			return true
		}
	}
	var frame [MaxChannels]float32
	if ch == 1 {
		s := v.in[v.inPos]
		frame[0], frame[1] = s, s
	} else {
		copy(frame[:ch], v.in[v.inPos:v.inPos+ch])
	}
	if st := v.st; st != nil {
		st.push(st.tag0 + float64(v.inPos/ch)*st.tagStep)
	}
	v.inPos += ch
	v.shiftFrame(frame)
	return true
}

func (v *voice) shift(l, r float32) {
	v.hist[0], v.hist[1], v.hist[2] = v.hist[1], v.hist[2], v.hist[3]
	v.hist[3] = [MaxChannels]float32{l, r}
	v.idx++
}

func (v *voice) shiftZero() {
	v.hist[0], v.hist[1], v.hist[2] = v.hist[1], v.hist[2], v.hist[3]
	v.hist[3] = [MaxChannels]float32{}
	v.idx++
}

func (v *voice) shiftFrame(frame [MaxChannels]float32) {
	v.hist[0], v.hist[1], v.hist[2] = v.hist[1], v.hist[2], v.hist[3]
	v.hist[3] = frame
	v.idx++
}

// gains returns the matrix of the voice's volume and pan, and the master
// volume.
func (v *voice) gains(master float64) [4]float32 {
	g := v.volume * master
	if !v.playing {
		g = 0
	}
	if v.mono() {
		// Equal power, the middle as decoded.
		x := (v.pan + 1) / 2 * math.Pi / 2
		return [4]float32{float32(g * math.Sqrt2 * math.Cos(x)), 0, 0, float32(g * math.Sqrt2 * math.Sin(x))}
	}
	// Web Audio's StereoPannerNode for stereo input.
	if v.pan == 0 {
		fg := float32(g)
		return [4]float32{fg, 0, 0, fg}
	}
	if v.pan < 0 {
		x := (v.pan + 1) * math.Pi / 2
		return [4]float32{float32(g), 0, float32(g * math.Cos(x)), float32(g * math.Sin(x))}
	}
	x := v.pan * math.Pi / 2
	return [4]float32{float32(g * math.Cos(x)), float32(g * math.Sin(x)), 0, float32(g)}
}

// retarget ramps the gains to t from now.
func (v *voice) retarget(t [4]float32) {
	switch {
	case v.snap:
		v.snap, v.fadeIn, v.fadeInDur = false, false, 0
		v.fadePos, v.fadeFrames = 0, 0
		v.gain, v.target, v.rampLeft = t, t, 0
		return
	case v.fadeIn:
		v.fadeIn = false
		if d := v.fadeInDur; d > 0 {
			v.fadeInDur = 0
			v.fadePos = 0
			v.fadeFrames = max(int(math.Round(d.Seconds()*float64(sampleRate))), rampFrames)
			v.gain, v.target, v.rampLeft = t, t, 0
			return
		}
		v.fadePos, v.fadeFrames = 0, 0
		v.gain = [4]float32{}
	case t == v.target:
		return
	}
	v.target = t
	ramp := max(rampFrames, v.joinRamp)
	v.joinRamp = 0
	for i := range t {
		v.step[i] = (t[i] - v.gain[i]) / float32(ramp)
	}
	v.rampLeft = ramp
}

// mix adds the voice's next frames to out, which the output mixes from
// its frame at, and reports whether it is still active: false once at its
// end, or faded out.
func (v *voice) mix(out []float32, master float64, at, heard int64) bool {
	_, ok := v.render(out, master, at, heard)
	return ok
}

// play adds the voice's next frames to out and returns how many it moved
// through its source for, and whether it is still active.
func (v *voice) play(out []float32, master float64) (int, bool) {
	if selected.owner != nil {
		if !v.playing || !v.exact(selected) {
			return 0, false
		}
		// A direct stream never passes through a gain ramp, including after
		// pause, device changes or a seek.
		v.snap = true
		master = 1
	}
	v.retarget(v.gains(master))
	// At the output's rate, step is 1 and phase stays whole, where the
	// spline gives the frame itself: the source plays as decoded.
	step := v.rate / float64(sampleRate) * v.speed
	if v.st != nil && v.st.on {
		// Stretched to the speed already.
		step = v.rate / float64(sampleRate)
	}
	if outChannels != channels || v.ch > channels {
		if step == 1 && v.ch == outChannels && v.layout == outLayout && v.st == nil && v.end < 0 &&
			v.rampLeft == 0 && v.fadeFrames == 0 && v.playing &&
			v.gain[1] == 0 && v.gain[2] == 0 && v.gain[0] == v.gain[3] && v.phase == 1 {
			return v.playMulti1x1(out)
		}
		return v.playMultiSlow(out, step)
	}
	// Fast path for the common 1:1 stereo case: unity step, no resampling,
	// no pan cross-mix, no active gain ramp or fade-in.
	if step == 1 && !v.mono() && v.st == nil && v.end < 0 &&
		v.rampLeft == 0 && v.fadeFrames == 0 && v.playing &&
		v.gain[1] == 0 && v.gain[2] == 0 && v.phase == 1 {
		return v.playStereo1x1(out)
	}
	return v.playSlow(out, step)
}

func (v *voice) playMulti1x1(out []float32) (int, bool) {
	ch := v.ch
	g := v.gain[0]
	i := 0
	for i < len(out) {
		avail := (v.inLen - v.inPos) / ch
		if avail == 0 {
			wantSamples := len(out) - i
			readCap := min(wantSamples, 2048*ch)
			if cap(v.in) < readCap {
				v.in = make([]float32, readCap)
			} else {
				v.in = v.in[:readCap]
			}
			n, ended := v.src.read(v.in)
			v.inPos, v.inLen = 0, n*ch
			if n == 0 {
				if !ended {
					return i / ch, true
				}
				v.end = v.idx + 3
				v.shiftZero()
				v.phase = 0
				rem, ok := v.playMultiSlow(out[i:], 1)
				return i/ch + rem, ok
			}
			avail = n
		}
		want := (len(out) - i) / ch
		m := min(want, avail)
		if m < 4 {
			rem, ok := v.playMultiSlow(out[i:], 1)
			return i/ch + rem, ok
		}
		in := v.in[v.inPos : v.inPos+m*ch]
		dst := out[i : i+m*ch]

		for c := range ch {
			dst[c] += v.hist[2][c] * g
			dst[ch+c] += v.hist[3][c] * g
		}
		body := (m - 2) * ch
		for k := 0; k < body; k++ {
			dst[k+2*ch] += in[k] * g
		}
		tail := (m - 4) * ch
		for hIdx := range 4 {
			copy(v.hist[hIdx][:ch], in[tail+hIdx*ch:tail+(hIdx+1)*ch])
		}
		v.inPos += m * ch
		v.idx += int64(m)
		i += m * ch
	}
	return len(out) / ch, true
}

func (v *voice) playMultiSlow(out []float32, step float64) (int, bool) {
	oc := outChannels
	sc := v.ch
	var routes [MaxChannels]speakerRoute
	if sc > channels && oc > channels && v.layout != outLayout {
		routes = speakerRoutes(v.layout, outLayout)
	}
	for i := 0; i < len(out); i += oc {
		for v.phase >= 1 {
			if !v.next() {
				return i / oc, true
			}
			v.phase--
		}
		if v.ended() {
			v.atEnd = v.atEnd || v.playing
			v.playing = false
			return i / oc, false
		}
		if v.rampLeft > 0 {
			for k := range v.gain {
				v.gain[k] += v.step[k]
			}
			v.rampLeft--
			if v.rampLeft == 0 {
				v.gain = v.target
			}
		} else if !v.playing {
			v.fadePos, v.fadeFrames = 0, 0
			return i / oc, false
		}
		fade := float32(1)
		if v.fadeFrames > 0 {
			fade = float32(0.5 - 0.5*math.Cos(math.Pi*float64(v.fadePos)/float64(v.fadeFrames)))
			v.fadePos++
			if v.fadePos >= v.fadeFrames {
				v.fadePos, v.fadeFrames = 0, 0
			}
		}

		var s [MaxChannels]float32
		t := float32(v.phase)
		h := &v.hist
		if t == 0 {
			for c := range sc {
				s[c] = h[1][c]
			}
		} else {
			for c := range sc {
				s[c] = catmullRom(t, h[0][c], h[1][c], h[2][c], h[3][c])
			}
		}

		switch {
		case sc == oc && v.layout == outLayout:
			// Exact discrete multichannel pass-through (e.g. 5.1 -> 5.1, 7.1 -> 7.1).
			g := 0.5 * (v.gain[0] + v.gain[3]) * fade
			for c := range oc {
				out[i+c] += s[c] * g
			}
		case sc <= 2 && oc >= 2:
			// Mono or stereo voice mixed into front L/R of a multichannel output.
			l, r := s[0], s[1]
			if sc == 1 {
				r = l
			}
			out[i] += (l*v.gain[0] + r*v.gain[2]) * fade
			out[i+1] += (l*v.gain[1] + r*v.gain[3]) * fade
		case oc == channels && (sc == 6 || sc == 8 || sc == 12):
			// Lo/Ro with headroom for all non-LFE pairs, including heights.
			const mix = float32(.70710678)
			lo, ro := s[0]+mix*s[2], s[1]+mix*s[2]
			for j := 4; j < sc; j += 2 {
				lo += mix * s[j]
				ro += mix * s[j+1]
			}
			norm := 1 / (1 + mix*float32(sc/2-1))
			out[i] += (lo*v.gain[0] + ro*v.gain[2]) * fade * norm
			out[i+1] += (lo*v.gain[1] + ro*v.gain[3]) * fade * norm
		case sc == 6 || sc == 8 || sc == 12:
			g := 0.5 * (v.gain[0] + v.gain[3]) * fade
			for c, r := range routes[:sc] {
				out[i+r.index] += s[c] * g * r.gain
			}
		case oc == 2:
			// Unknown multichannel order. Play front L/R.
			out[i] += (s[0]*v.gain[0] + s[1]*v.gain[2]) * fade
			out[i+1] += (s[0]*v.gain[1] + s[1]*v.gain[3]) * fade
		default:
			// Generic N -> M routing (copy common prefix channels).
			g := 0.5 * (v.gain[0] + v.gain[3]) * fade
			for c := range min(sc, oc) {
				out[i+c] += s[c] * g
			}
		}
		v.phase += step
	}
	return len(out) / oc, true
}

func (v *voice) playStereo1x1(out []float32) (int, bool) {
	g0, g3 := v.gain[0], v.gain[3]
	i := 0
	for i < len(out) {
		avail := (v.inLen - v.inPos) / 2
		if avail == 0 {
			wantSamples := len(out) - i
			readCap := min(wantSamples, 2048*2)
			if cap(v.in) < readCap {
				v.in = make([]float32, readCap)
			} else {
				v.in = v.in[:readCap]
			}
			n, ended := v.src.read(v.in)
			v.inPos, v.inLen = 0, n*2
			if n == 0 {
				if !ended {
					return i / 2, true
				}
				v.end = v.idx + 3
				v.shift(0, 0)
				v.phase = 0
				rem, ok := v.playSlow(out[i:], 1)
				return i/2 + rem, ok
			}
			avail = n
		}
		want := (len(out) - i) / 2
		m := min(want, avail)
		if m < 4 {
			rem, ok := v.playSlow(out[i:], 1)
			return i/2 + rem, ok
		}
		in := v.in[v.inPos : v.inPos+m*2]
		dst := out[i : i+m*2]
		_ = in[m*2-1]
		_ = dst[m*2-1]

		dst[0] += v.hist[2][0] * g0
		dst[1] += v.hist[2][1] * g3
		dst[2] += v.hist[3][0] * g0
		dst[3] += v.hist[3][1] * g3

		body := (m - 2) * 2
		for k := 0; k < body; k += 2 {
			dst[k+4] += in[k] * g0
			dst[k+5] += in[k+1] * g3
		}

		tail := (m - 4) * 2
		v.hist[0][0], v.hist[0][1] = in[tail], in[tail+1]
		v.hist[1][0], v.hist[1][1] = in[tail+2], in[tail+3]
		v.hist[2][0], v.hist[2][1] = in[tail+4], in[tail+5]
		v.hist[3][0], v.hist[3][1] = in[tail+6], in[tail+7]
		v.inPos += m * 2
		v.idx += int64(m)
		i += m * 2
	}
	return len(out) / 2, true
}

func (v *voice) playSlow(out []float32, step float64) (int, bool) {
	for i := 0; i < len(out); i += 2 {
		for v.phase >= 1 {
			if !v.next() {
				// The stream is late: silence until it catches up.
				return i / 2, true
			}
			v.phase--
		}
		if v.ended() {
			v.atEnd = v.atEnd || v.playing
			v.playing = false
			return i / 2, false
		}
		if v.rampLeft > 0 {
			for k := range v.gain {
				v.gain[k] += v.step[k]
			}
			v.rampLeft--
			if v.rampLeft == 0 {
				v.gain = v.target
			}
		} else if !v.playing {
			// Faded out.
			v.fadePos, v.fadeFrames = 0, 0
			return i / 2, false
		}
		l, r := v.sample()
		sl := l*v.gain[0] + r*v.gain[2]
		sr := l*v.gain[1] + r*v.gain[3]
		if v.fadeFrames > 0 {
			f := float32(0.5 - 0.5*math.Cos(math.Pi*float64(v.fadePos)/float64(v.fadeFrames)))
			sl *= f
			sr *= f
			v.fadePos++
			if v.fadePos >= v.fadeFrames {
				v.fadePos, v.fadeFrames = 0, 0
			}
		}
		out[i] += sl
		out[i+1] += sr
		v.phase += step
	}
	return len(out) / 2, true
}

func catmullRom(t, p0, p1, p2, p3 float32) float32 {
	return p1 + 0.5*t*(p2-p0+t*(2*p0-5*p1+4*p2-p3+t*(3*(p1-p2)+p3-p0)))
}

// sample interpolates between the second and third frames with a
// Catmull-Rom spline.
func (v *voice) sample() (l, r float32) {
	t := float32(v.phase)
	h := &v.hist
	if t == 0 {
		return h[1][0], h[1][1]
	}
	return catmullRom(t, h[0][0], h[1][0], h[2][0], h[3][0]),
		catmullRom(t, h[0][1], h[1][1], h[2][1], h[3][1])
}

// mix fills out, interleaved stereo, with the voices playing, and reports
// whether any is.
func mix(out []float32) bool {
	mu.Lock()
	defer mu.Unlock()
	return mixLocked(out)
}

// mixLocked is mix, under mu.
func mixLocked(out []float32) bool { return mixVoices(out, false) }

// mixFadingOut fills out with the voices that play no more, fading out,
// and leaves those playing where they are: what the output mixes before
// it opens again at another rate, so that a song stopped for the next
// fades out as it would have, rather than being cut where it was.
func mixFadingOut(out []float32) {
	mu.Lock()
	defer mu.Unlock()
	if testMode {
		clear(out)
		return
	}
	mixVoices(out, true)
}

// mixVoices mixes the voices into out, or with fading only those that
// play no more, and reports whether any is left. Under mu.
func mixVoices(out []float32, fading bool) bool {
	clear(out)
	at, h := mixed, heard()
	if draining {
		// Retire frames heard while the decoder stalled before accounting
		// for the first new write. Don't put them back on a later pause.
		unheard, draining = mixed-h, false
	}
	n := 0
	for _, v := range voices {
		if fading && v.playing && !v.closed {
			voices[n] = v
			n++
			continue
		}
		if v.closed {
			v.retire()
			continue
		}
		v.cut = false
		if v.link != nil && v.playing && !v.loop {
			next := v.link.mix(out, volume, at, h)
			if next != v {
				v.retire()
				if next == nil {
					continue
				}
				v = next
			}
		} else if !v.mix(out, volume, at, h) {
			v.retire()
			continue
		}
		if v.atEnd {
			v.retire()
			continue
		}
		voices[n] = v
		n++
	}
	clear(voices[n:])
	voices = voices[:n]
	f := int64(len(out) / outChannels)
	mixed += f
	unheard = min(unheard+f, held)
	if smoothClock {
		mixAt = time.Now()
		mixFrames = f
	}
	for i, s := range out {
		out[i] = min(max(s, -1), 1)
	}
	return n > 0
}

func (v *voice) retire() {
	if v.atEnd {
		v.atEnd = false
		for _, l := range v.onEnd {
			go l.fn()
		}
	}
	v.active = false
	if v.orphan {
		v.close()
	}
}
