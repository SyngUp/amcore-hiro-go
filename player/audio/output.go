package audio

import (
	"errors"
	"math"
	"runtime"
	"sync"
	"time"
)

// A device is the system's audio output, opened by openDevice to hold
// about ahead of what is heard, and to take frames at rate.
type device interface {
	// write plays interleaved stereo frames after those written before,
	// waiting while the device holds enough already. An error closes the
	// device, and the output opens it again.
	write(samples []float32) error
	close()
}

// A presentationClock can start its device with silence and predict when
// the first frame of the next write will be heard. Called outside mu.
// A zero time requests reopening a device whose timeline was reset.
type presentationClock interface {
	nextWriteTime(scratch []float32) (time.Time, error)
}

// A flusher is a device that can stop at once: flush fades out what it
// plays over a few tens of milliseconds and drops what it holds, and what
// is written next is heard as soon as it is written. It returns how long
// what it played went on being heard, fading.
type flusher interface {
	flush() (faded time.Duration, err error)
}

// A latencySetter adjusts its buffered lead time on the fly without closing
// and reopening the audio device (avoiding dropouts on latency transitions).
type latencySetter interface {
	setLatency(l Latency)
}

// A parker is notified when a flushing device enters or leaves parked wait
// (nothing playing). Seeks flush without entering wait, so park is called only
// for real pauses and subsequent resumes.
type parker interface {
	setParked(paused bool)
}

// A holder is a device that knows how many frames it holds, written and
// not yet heard, just after it took a write, and whether it is sure of
// them: one that measures them is only after a while. A device without it
// is taken to hold what it was opened to, which the Audio Queue holds more
// than: a player's position ran some 20 ms ahead of what was heard.
type holder interface {
	holds() (frames int64, sure bool)
}

// A smoothClocker is a real-time OS audio device whose playback position
// advances steadily between write() calls, allowing Position() to interpolate
// smoothly even with larger output buffers.
type smoothClocker interface {
	smoothClock() bool
}

// heldBy returns the frames a device holds ahead of what is heard, on
// average, which holds frames after a write of n: the output mixes the
// next n at once, and the device plays as many while that write waits.
func heldBy(holds int64, n int, smooth bool) int64 {
	if smooth {
		return holds + int64(n)
	}
	return holds + int64(n)/2
}

// idleClose is how long the output stays open with nothing playing (under mu in tests).
var idleClose = 5 * time.Second

func idleCloseDuration() time.Duration {
	mu.Lock()
	d := idleClose
	mu.Unlock()
	return d
}

// deviceCheck is how often the output looks for the system's output device
// changing, to open again on the new one and set it to the music's rate.
const deviceCheck = time.Second

const (
	retryBackoffInitial = 2 * time.Second
	retryBackoffMax     = 30 * time.Second
)

// retryBackoff returns the capped exponential delay before retrying a failed
// output open: 2s, 4s, 8s, 16s, 30s, ...
func retryBackoff(failures int) time.Duration {
	if failures <= 1 {
		return retryBackoffInitial
	}
	d := retryBackoffInitial
	for i := 1; i < failures; i++ {
		if d >= retryBackoffMax/2 {
			return retryBackoffMax
		}
		d *= 2
	}
	return d
}

var (
	openOutput         = openDevice // tests replace them
	openOutputChannels = openDeviceChannels
	restoreDevice      = restoreDeviceRate
	currentDevice      = outputDevice
	// parkFor is the clock a device holding nothing waits by.
	parkFor = func(d time.Duration) <-chan time.Time { return time.After(d) }
	// standIn is the device that plays nothing in place of one that
	// didn't open, or opened and wouldn't play (under mu).
	standIn = func(retry bool, rate int) device { return newNullDevice(retry, rate) }
	// retryDelay maps consecutive open failures to the next retry delay (under mu).
	retryDelay = retryBackoff

	wake     = make(chan struct{}, 1)
	runOnce  sync.Once
	testMode bool // tests mix by hand
)

// wakeOutput starts the output, or tells it a voice started. The caller
// holds mu.
func wakeOutput() {
	if testMode {
		return
	}
	runOnce.Do(func() { go run() })
	signalOutput()
}

func signalOutput() {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func active() bool {
	mu.Lock()
	defer mu.Unlock()
	return (len(voices) > 0 || pending != nil) && !testMode
}

// Why mixFor didn't mix.
type reopen int

const (
	mixing       reopen = iota
	stop                // tests mix by hand, or the latency or the device's setting changed
	rateChanged         // the newest player playing is of another rate
	flushPending        // a cut raced the check at the top of the output loop
	needClock           // a live start needs a fresh device timestamp
	waitForPCM          // wait for the decoder, not a queue of artificial silence
)

// reopens counts the times the output was told to open again for a
// setting of its device, under mu.
var reopens int

// mixFor mixes into buf for an output open at latency lat, rate and layout the
// gen-th time it was told to open, and reports whether anything plays; it
// mixes nothing, and says why, once the output is to open again.
func mixFor(buf []float32, lat Latency, rate int, layout speakerLayout, gen int, started, liveLatency bool, clock presentationClock, heard time.Time) (busy bool, why reopen) {
	mu.Lock()
	defer mu.Unlock()
	if testMode || (!liveLatency && latency != lat) || reopens != gen {
		return false, stop
	}
	if flushAsked {
		return false, flushPending
	}
	wr, wl := wantedFormat()
	if wr != rate || wl != layout {
		return false, rateChanged
	}
	return mixIfReadyLocked(buf, started, clock, heard)
}

func mixIfReadyLocked(buf []float32, started bool, clock presentationClock, heard time.Time) (bool, reopen) {
	if flushes && len(voices) == 1 {
		v := voices[0]
		// Don't queue silence behind a successful first write while waiting
		// for the next packet. This applies to the whole stream, not just a cut.
		if v.playing && !v.closed {
			if s, ok := v.src.(*stream); ok && !s.linear {
				n := len(buf) / outChannels
				need := int(math.Ceil(float64(n)*v.rate*v.speed/float64(sampleRate))) + 3
				if !s.readyForWrite(need - (v.inLen-v.inPos)/v.ch) {
					draining = started
					return false, waitForPCM
				}
			}
		}
	}
	// A priming decoder must be able to supply a full write before the
	// device clock starts. Waiting afterwards would invalidate the timestamp.
	for _, v := range voices {
		if v.playing && !v.closed && !v.syncAt.IsZero() {
			if clock != nil {
				return false, needClock
			}
			v.alignStart(heard)
		}
	}
	return mixLocked(buf), mixing
}

// The device open, under mu: whether it can stop at once (flusher), and
// whether a player asked it to (PauseAtOnce).
var (
	flushes    bool
	flushAsked bool
	flushWake  = make(chan struct{}, 1)
)

// Under mu. Wake a parked output and interrupt browser credit backpressure.
func requestFlush() {
	flushAsked = true
	select {
	case flushWake <- struct{}{}:
	default:
	}
	signalOutput()
}

// setFlushes tells the mixer whether the device open can stop at once.
func setFlushes(can bool) {
	mu.Lock()
	defer mu.Unlock()
	flushes, flushAsked = can, false
	select {
	case <-flushWake:
	default:
	}
}

// takeFlush reports whether a player asked the device to stop at once,
// once for each time one did.
func takeFlush() bool {
	mu.Lock()
	defer mu.Unlock()
	asked := flushAsked
	flushAsked = false
	if asked {
		select {
		case <-flushWake:
		default:
		}
	}
	return asked
}

// parkedFor says what a device holding nothing does next, open at latency
// lat, rate and layout the gen-th time: wait, while no player plays, or open
// again, as mixFor would have it; else it mixes on.
func parkedFor(lat Latency, rate int, layout speakerLayout, gen int, liveLatency bool) (wait, reopen bool) {
	mu.Lock()
	defer mu.Unlock()
	if testMode || (!liveLatency && latency != lat) || reopens != gen {
		return false, true
	}
	wr, wl := wantedFormat()
	if wr != rate || wl != layout {
		return false, true
	}
	for _, v := range voices {
		if v.playing && !v.closed {
			return false, false
		}
	}
	return true, false
}

// outputFormat returns the (rate, layout) for the output to open at, and how
// many times it was told to open again.
func outputFormat() (rate int, layout speakerLayout, gen int) {
	mu.Lock()
	defer mu.Unlock()
	r, c := wantedFormat()
	return r, c, reopens
}

// run opens the device while anything plays, and mixes into it.
func run() {
	// Devices that need it, as COM's, stay on one thread.
	runtime.LockOSThread()
	// failed is why the device last opened played nothing: it opened, and
	// then took less than it holds before it failed, as the Audio Queue of
	// a Mac with no output does when it is started. Opened again at once
	// it would fail again, each time with a quarter of a second of the
	// music, which then played out in a moment; so it is stood in for, as
	// one that didn't open.
	var failed error
	retryFailures := 0
	lastGen := 0
	for {
		for !active() {
			<-wake
		}
		// rate is what the music asks for, opened what the device runs at:
		// one that won't run at the music's rate plays it resampled, at
		// the rate it ran at before.
		lat := outputLatency()
		rate, requested, gen := outputFormat()
		if gen != lastGen {
			retryFailures = 0
			lastGen = gen
		}
		route, change := outputPlan()
		if route.rate != 0 {
			rate = route.rate
		}
		if route.owner != nil {
			requested = stereoLayout
		}
		if change != nil {
			failed = nil
			retryFailures = 0
			if change.initial != 0 {
				rate, requested = defaultRate, change.initial
			}
		}
		opened := rate
		actual := requested
		// Capture the default before opening it. A change between the
		// backend's device selection and return must trigger a reopen too.
		seen := uint32(0)
		if route.id == "" {
			seen = currentDevice()
		}
		var (
			dev device
			n   int
			err error
		)
		if failed != nil {
			err, failed = failed, nil
		} else {
			dev, n, err = openRoute(route, lat.ahead(), rate, requested)
			if err != nil && route.owner == nil && !errors.Is(err, errUnsupported) && !errors.Is(err, errBackendUnavailable) {
				// If multichannel open fails (e.g. 2ch-only headphones/DAC),
				// fall back to stereo and fold down in the mixer.
				if requested != stereoLayout {
					actual = stereoLayout
					dev, n, err = openRoute(route, lat.ahead(), rate, actual)
				}
				if err != nil && rate != defaultRate && !errors.Is(err, errBackendUnavailable) {
					opened = defaultRate
					dev, n, err = openRoute(route, lat.ahead(), opened, actual)
				}
			}
		}
		if !commitRoute(route, change, dev, opened, actual, err) {
			if dev != nil {
				dev.close()
			}
			continue
		}
		if err != nil && (route.id != "" || runtime.GOOS == "js") {
			// Never drain a pinned route or a browser awaiting user
			// activation into the silent fallback.
			setDeviceOutputErr(route.id, err)
			wait := time.Second
			if runtime.GOOS != "js" {
				retryFailures++
				wait = nextRetryDelay(retryFailures)
			}
			timer := time.NewTimer(wait)
			select {
			case <-wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		if err != nil {
			retry := !errors.Is(err, errUnsupported)
			var delay time.Duration
			if retry {
				retryFailures++
				delay = nextRetryDelay(retryFailures)
			}
			actual = stereoLayout
			dev, n = newStandIn(retry, opened), nullFrames(opened)
			if retry {
				if rd, ok := dev.(interface{ setRetryDelay(time.Duration) }); ok {
					rd.setRetryDelay(delay)
				}
			}
			setFormat(opened, actual, n)
			setFallbackOutputErr(route.id, opened, actual, err)
			// It holds nothing: what it takes is heard as it takes it.
			setHeld(0, false)
		} else {
			setFormat(opened, actual, n)
		}
		// What the device holds, as it says, or else as it was asked to;
		// one not sure yet is asked again as it plays.
		held, sure := int64(lat.ahead())*int64(opened)/int64(time.Second), true
		h, _ := dev.(holder)
		sc, _ := dev.(smoothClocker)
		smooth := err == nil && sc != nil && sc.smoothClock()
		if err == nil {
			if h != nil {
				var frames int64
				frames, sure = h.holds()
				held = heldBy(frames, n, smooth)
			} else if smooth {
				held += int64(n)
			}
			setHeld(held, smooth)
		} else {
			setHeld(0, false)
		}
		buf := make([]float32, n*actual.channels())
		// written is the frames the device took, for one that fails.
		real, written := err == nil, int64(0)
		idle, idled, checked := time.Duration(0), false, time.Duration(0)
		per := frames(int64(n), opened)
		clock, _ := dev.(presentationClock)
		f, _ := dev.(flusher)
		ls, _ := dev.(latencySetter)
		pk, _ := dev.(parker)
		// AudioQueue holds the initial writes without playing any of them
		// until it has filled all buffers, including after a flush.
		pre, _ := dev.(interface{ prefilling() bool })
		setFlushes(f != nil && err == nil)
		// parked is the device holding nothing, after it stopped at once:
		// it is written no silence, so that what plays next is heard as
		// soon as it's mixed, not behind what the device holds ahead.
		// empty is its holding nothing still, until it is written to.
		parked, empty := false, false
		parkedNotified := false
		defaultChanged := false
		for {
			if ls != nil {
				if curLat := outputLatency(); curLat != lat {
					lat = curLat
					ls.setLatency(lat)
				}
			}
			if takeFlush() && f != nil {
				faded, err := f.flush()
				if err != nil {
					break
				}
				rewindHeard(int64(faded) * int64(opened) / int64(time.Second))
				parked, empty = true, true
			}
			if parked {
				// Until something plays, or the device has been idle
				// for as long as it stays open.
				if wait, reopen := parkedFor(lat, rate, requested, gen, ls != nil); reopen {
					break
				} else if wait {
					if pk != nil && !parkedNotified {
						pk.setParked(true)
						parkedNotified = true
					}
					idleLimit := idleCloseDuration()
					start := time.Now()
					select {
					case <-wake:
					case <-parkFor(idleLimit - idle):
						idle = idleLimit
					}
					if idle += time.Since(start); idle >= idleLimit {
						idled = true
						break
					}
					if route.id == "" && currentDevice() != seen {
						defaultChanged = true
						break
					}
					continue
				}
				if pk != nil && parkedNotified {
					pk.setParked(false)
					parkedNotified = false
				}
				parked = false
			}
			busy, why := mixFor(buf, lat, rate, requested, gen, pre == nil || !pre.prefilling(), ls != nil, clock, time.Time{})
			if why == needClock {
				heard, err := clock.nextWriteTime(buf)
				if err != nil {
					setDeviceOutputErr(route.id, err)
					failed = err
					rewindHeard(0)
					break
				}
				if heard.IsZero() {
					// Drop only frames held by the old queue. The pending live
					// voice has not written to it yet and keeps its anchor.
					rewindHeard(0)
					break
				}
				// A seek, stop or format change may have raced the device start.
				busy, why = mixFor(buf, lat, rate, requested, gen, pre == nil || !pre.prefilling(), ls != nil, nil, heard)
			}
			if why == flushPending {
				continue
			}
			if why == waitForPCM {
				select {
				case <-wake:
				case <-time.After(250 * time.Millisecond): // recheck route/close even without decoder progress
				}
				continue
			}
			if why == rateChanged {
				// What the device holds of the song before, and its fading
				// out if it was stopped for this one, is heard before the
				// device closes, which would drop it. One silent for as
				// long as it holds, or holding nothing, has nothing left
				// to wait for.
				for left := lat.ahead() - idle; left > 0 && !empty; left -= per {
					mixFadingOut(buf)
					if dev.write(buf) != nil {
						break
					}
				}
			}
			if why != mixing {
				break
			}
			if err := dev.write(buf); err != nil {
				// Lost, or a null device trying the real one again; or
				// one that never played, whose players go back to where
				// they were before it took anything of them.
				if real {
					setDeviceOutputErr(route.id, err)
					if written < held {
						failed = err
					}
					rewindHeard(0)
				}
				break
			}
			written += int64(n)
			if real && retryFailures > 0 && written >= held {
				retryFailures = 0
			}
			empty = false
			if !sure {
				var frames int64
				if frames, sure = h.holds(); heldBy(frames, n, smooth) != held {
					held = heldBy(frames, n, smooth)
					changeHeld(held)
				}
			}
			if busy {
				idle = 0
			} else if idle += per; idle >= idleCloseDuration() {
				idled = true
				break
			}
			if checked += per; checked >= deviceCheck {
				checked = 0
				if route.id == "" && currentDevice() != seen {
					defaultChanged = true
					break
				}
			}
		}
		setFlushes(false)
		mu.Lock()
		switching := defaultChanged || gen != reopens
		mu.Unlock()
		if switching || idled {
			retryFailures = 0
		}
		if switching && real {
			rewindHeard(0)
		}
		dev.close()
		clearWriteFrames()
		routeClosed()
		if idled {
			restoreDevice()
		}
	}
}

func newStandIn(retry bool, rate int) device {
	mu.Lock()
	fn := standIn
	mu.Unlock()
	return fn(retry, rate)
}

func nextRetryDelay(failures int) time.Duration {
	mu.Lock()
	fn := retryDelay
	mu.Unlock()
	if fn == nil {
		return retryBackoff(failures)
	}
	return fn(failures)
}

// RestoreDevice puts the system's output device back at the rate it had
// before the output set it to the music's (devicerate.go), as the app
// quits. Only macOS sets it.
func RestoreDevice() { restoreDevice() }

var (
	errUnsupported        = errors.New("audio: no audio output on this platform")
	errBackendUnavailable = errors.New("audio: audio backend unavailable")
)

// nullFrames returns how many frames a null device takes at a time at
// rate: 10 ms.
func nullFrames(rate int) int { return rate / 100 }

// A nullDevice plays nothing, on time: players still end when they would
// have. One standing in for a device that failed to open fails after a
// while, so that the output tries the device again.
type nullDevice struct {
	rate  int
	next  time.Time
	retry time.Time
	// now and sleep are its clock, which tests replace.
	now   func() time.Time
	sleep func(time.Duration)
}

func newNullDevice(retry bool, rate int) *nullDevice {
	d := &nullDevice{rate: rate, next: time.Now(), now: time.Now, sleep: time.Sleep}
	if retry {
		d.retry = d.next.Add(retryBackoffInitial)
	}
	return d
}

func (d *nullDevice) setRetryDelay(delay time.Duration) {
	if delay <= 0 {
		d.retry = time.Time{}
		return
	}
	d.retry = d.next.Add(delay)
}

var errRetry = errors.New("audio: try the device again")

func (d *nullDevice) write(samples []float32) error {
	now := d.now()
	if !d.retry.IsZero() && now.After(d.retry) {
		return errRetry
	}
	if now.Sub(d.next) > 100*time.Millisecond {
		// Behind, as after a sleep: don't hurry to catch up.
		d.next = now
	}
	d.next = d.next.Add(frames(int64(len(samples)/channels), d.rate))
	d.sleep(d.next.Sub(d.now()))
	return nil
}

func (d *nullDevice) close() {}
