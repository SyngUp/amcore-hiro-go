package audio

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetryBackoffSequence(t *testing.T) {
	t.Parallel()

	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, w := range want {
		failures := i + 1
		if got := retryBackoff(failures); got != w {
			t.Fatalf("retryBackoff(%d) = %v, want %v", failures, got, w)
		}
	}
	if got := retryBackoff(0); got != 2*time.Second {
		t.Fatalf("retryBackoff(0) = %v, want 2s", got)
	}
}

func TestOnOutputErrorOrderingDeduplicationAndUnsubscribe(t *testing.T) {
	setup(t)

	var (
		muGot sync.Mutex
		got   []string
		done  = make(chan struct{}, 8)
	)
	off := OnOutputError(func(err error) {
		muGot.Lock()
		if err == nil {
			got = append(got, "<nil>")
		} else {
			got = append(got, err.Error())
		}
		muGot.Unlock()
		done <- struct{}{}
	})
	defer off()

	e1 := errors.New("pulse offline")
	e2 := errors.New("alsa timed out")
	setErr(e1)
	setErr(errors.New("pulse offline")) // duplicate message must not spam
	setErr(e2)
	setErr(nil)
	setErr(nil) // duplicate nil must not fire

	for range 3 {
		waitFor(t, "output error notification", done)
	}
	// Give any stray goroutine a moment to settle, then assert exact sequence.
	time.Sleep(20 * time.Millisecond)
	muGot.Lock()
	snapshot := append([]string(nil), got...)
	muGot.Unlock()
	if len(snapshot) != 3 || snapshot[0] != "pulse offline" || snapshot[1] != "alsa timed out" || snapshot[2] != "<nil>" {
		t.Fatalf("notifications = %v, want [pulse offline, alsa timed out, <nil>]", snapshot)
	}

	// Unregistering must suppress further notifications.
	off()
	setErr(errors.New("after off"))
	time.Sleep(20 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("received notification after off()")
	default:
	}
	setErr(nil)
}

// Regression test for R6: asynchronous output error events must carry the
// DeviceID and Fallback status captured at the moment the error occurred, even
// if an earlier listener blocks while the output switches to another device.
func TestOnOutputErrorStatusCapturesOccurrenceSnapshotDuringBlockedListener(t *testing.T) {
	setup(t)

	blockerEntered := make(chan struct{})
	releaseBlocker := make(chan struct{})
	var blockOnce sync.Once
	offBlocker := OnOutputErrorStatus(func(ev OutputErrorSnapshot) {
		if ev.Err != nil && ev.Err.Error() == "park-dispatcher" {
			blockOnce.Do(func() {
				close(blockerEntered)
				<-releaseBlocker
			})
		}
	})
	defer offBlocker()

	gotCh := make(chan OutputErrorSnapshot, 8)
	offObs := OnOutputErrorStatus(func(ev OutputErrorSnapshot) {
		gotCh <- ev
	})
	defer offObs()

	// Park the dispatcher goroutine inside the first listener.
	setDeviceOutputErr("", errors.New("park-dispatcher"))
	waitFor(t, "blocker listener to pause dispatcher", blockerEntered)

	// While delivery is blocked: (1) default device degrades to null fallback,
	// then (2) output switches to pulse:B and recovers.
	errRefused := errors.New("audio: PulseAudio: Connection refused")
	setFallbackOutputErr("", defaultRate, stereoLayout, errRefused)

	mu.Lock()
	status = OutputStatus{
		DeviceID:   "pulse:B",
		Backend:    "pulse",
		Format:     "float32",
		SampleRate: defaultRate,
		Channels:   2,
		Active:     true,
	}
	start := recordErrLocked(nil, status)
	mu.Unlock()
	if start {
		go dispatchErrNotifications()
	}

	close(releaseBlocker)

	// Expect exact occurrence-time snapshots in order:
	// 1. park-dispatcher on default
	ev0 := waitFor(t, "park event", gotCh)
	if ev0.Err == nil || ev0.Err.Error() != "park-dispatcher" {
		t.Fatalf("ev0 = %+v, want park-dispatcher", ev0)
	}
	// 2. refused on default with Fallback=true (NOT pulse:B / Fallback=false!)
	ev1 := waitFor(t, "degraded fallback event", gotCh)
	if !errors.Is(ev1.Err, errRefused) || ev1.Status.DeviceID != "" || !ev1.Status.Fallback || ev1.Status.Backend != "null" || ev1.Status.Active {
		t.Fatalf("ev1 = %+v, want occurrence-time snapshot (DeviceID='', Fallback=true, Backend='null', Active=false)", ev1)
	}
	// 3. recovery on pulse:B with Active=true, Fallback=false
	ev2 := waitFor(t, "recovery event", gotCh)
	if ev2.Err != nil || ev2.Status.DeviceID != "pulse:B" || ev2.Status.Fallback || !ev2.Status.Active {
		t.Fatalf("ev2 = %+v, want recovery snapshot on pulse:B", ev2)
	}
}

func TestOutputExponentialBackoffResetAndErrorExposure(t *testing.T) {
	setup(t)

	origOpen := openOutput
	origOpenCh := openOutputChannels
	origStandIn := standIn
	origRetryDelay := retryDelay

	var (
		openMu        sync.Mutex
		shouldFail    = true
		failErr       = errors.New("simulated PulseAudio refused")
		activeCloses  atomic.Int32
		activeOpens   atomic.Int32
		seenFailures  []int
		failEvents    = make(chan int, 16)
		appliedDelays = make(chan time.Duration, 16)
		recoveredCh   = make(chan struct{}, 4)
	)

	mu.Lock()
	retryDelay = func(failures int) time.Duration {
		openMu.Lock()
		seenFailures = append(seenFailures, failures)
		openMu.Unlock()
		select {
		case failEvents <- failures:
		default:
		}
		// Keep real wall-clock waits short while verifying exact failure counter
		// progression and monotonic backoff calculation.
		return time.Duration(failures) * 15 * time.Millisecond
	}
	mu.Unlock()

	openOutput = func(_ time.Duration, rate int) (device, int, error) {
		openMu.Lock()
		fail := shouldFail
		err := failErr
		openMu.Unlock()
		if fail {
			return nil, 0, fmtErrBackend(err)
		}
		activeOpens.Add(1)
		d := tracked{newLoggedDevice(), &activeCloses}
		select {
		case recoveredCh <- struct{}{}:
		default:
		}
		return d, nullFrames(rate), nil
	}
	openOutputChannels = func(ahead time.Duration, rate int, _ speakerLayout) (device, int, error) {
		return openOutput(ahead, rate)
	}

	mu.Lock()
	standIn = func(retry bool, rate int) device {
		activeOpens.Add(1)
		return &trackedNull{nullDevice: newNullDevice(retry, rate), closes: &activeCloses, appliedCh: appliedDelays}
	}
	mu.Unlock()

	errNotifs := make(chan error, 8)
	offErr := OnOutputError(func(err error) {
		errNotifs <- err
	})

	t.Cleanup(func() {
		offErr()
		mu.Lock()
		testMode = true
		for _, v := range voices {
			v.close()
		}
		voices = nil
		selected, previous, status = route{}, route{}, OutputStatus{}
		retryDelay = origRetryDelay
		mu.Unlock()
		for start := time.Now(); activeCloses.Load() != activeOpens.Load(); time.Sleep(time.Millisecond) {
			signalOutput()
			if time.Since(start) > 10*time.Second {
				t.Error("output device never closed during cleanup")
				break
			}
		}
		openOutput = origOpen
		openOutputChannels = origOpenCh
		mu.Lock()
		standIn = origStandIn
		mu.Unlock()
		setErr(nil)
	})

	mu.Lock()
	testMode = false
	reopens++
	mu.Unlock()

	p := NewSound(defaultRate, 1, make([]float32, defaultRate*5)).NewPlayer().SetLoop(true)
	defer p.Close()
	p.Play()

	// Wait for 3 consecutive backed-off failures: 1 -> 2 -> 3, and verify each
	// delay was actually applied to the stand-in device.
	for want := 1; want <= 3; want++ {
		got := waitFor(t, "backed-off failure", failEvents)
		if got != want {
			t.Fatalf("failure count = %d, want %d", got, want)
		}
		wantDelay := time.Duration(want) * 15 * time.Millisecond
		if gotDelay := waitFor(t, "applied retry delay", appliedDelays); gotDelay != wantDelay {
			t.Fatalf("applied retry delay = %v, want %v", gotDelay, wantDelay)
		}
	}

	// Verify degraded status and error exposure (and single deduplicated notification).
	st := Status()
	if st.Active || !st.Fallback || st.Backend != "null" || st.Error == "" {
		t.Fatalf("degraded Status() = %+v, want Active=false Fallback=true Backend=null Error!=empty", st)
	}
	if Err() == nil {
		t.Fatal("Err() = nil while degraded, want non-nil")
	}
	firstNotif := waitFor(t, "initial OnOutputError", errNotifs)
	if firstNotif == nil {
		t.Fatal("first OnOutputError = nil, want error")
	}
	select {
	case extra := <-errNotifs:
		t.Fatalf("unexpected duplicate OnOutputError during retries: %v", extra)
	default:
	}

	// Calling Select(ctx, "") while degraded on System default must NOT short-circuit;
	// it must immediately retry, reset backoff, and recover once the backend is back.
	openMu.Lock()
	shouldFail = false
	openMu.Unlock()

	var o Output
	if err := o.Select(t.Context(), ""); err != nil {
		t.Fatalf("Select default recovery failed: %v", err)
	}
	waitFor(t, "device recovery", recoveredCh)
	recNotif := waitFor(t, "recovery OnOutputError(nil)", errNotifs)
	if recNotif != nil {
		t.Fatalf("recovery OnOutputError = %v, want nil", recNotif)
	}
	st = Status()
	if !st.Active || st.Fallback || st.Error != "" {
		t.Fatalf("recovered Status() = %+v, want Active=true Fallback=false Error=empty", st)
	}
	if Err() != nil {
		t.Fatalf("Err() after recovery = %v, want nil", Err())
	}

	// After recovery, a fresh failure must restart backoff from 1 (not 4).
	openMu.Lock()
	shouldFail = true
	openMu.Unlock()
	mu.Lock()
	reopens++
	mu.Unlock()
	signalOutput()

	nextFail := waitFor(t, "post-recovery failure", failEvents)
	if nextFail != 1 {
		t.Fatalf("failure count after recovery reset = %d, want 1", nextFail)
	}
	if gotDelay := waitFor(t, "post-recovery applied delay", appliedDelays); gotDelay != 15*time.Millisecond {
		t.Fatalf("post-recovery applied delay = %v, want 15ms", gotDelay)
	}
	p.Close()
}

func TestBackendUnavailableSkipsRedundantStereoAnd48kRetries(t *testing.T) {
	setup(t)

	origOpen := openOutput
	origOpenCh := openOutputChannels
	origStandIn := standIn
	origRetryDelay := retryDelay

	var (
		openCalls    atomic.Int32
		activeOpens  atomic.Int32
		activeCloses atomic.Int32
		stood        = make(chan struct{}, 2)
	)
	mu.Lock()
	retryDelay = func(int) time.Duration { return time.Hour }
	mu.Unlock()

	openOutput = func(time.Duration, int) (device, int, error) {
		openCalls.Add(1)
		return nil, 0, fmtErrBackend(errors.New("no daemon"))
	}
	openOutputChannels = func(time.Duration, int, speakerLayout) (device, int, error) {
		openCalls.Add(1)
		return nil, 0, fmtErrBackend(errors.New("no daemon"))
	}
	mu.Lock()
	standIn = func(retry bool, rate int) device {
		activeOpens.Add(1)
		select {
		case stood <- struct{}{}:
		default:
		}
		return &trackedNull{nullDevice: newNullDevice(retry, rate), closes: &activeCloses}
	}
	mu.Unlock()

	t.Cleanup(func() {
		mu.Lock()
		testMode = true
		for _, v := range voices {
			v.close()
		}
		voices = nil
		selected, previous, status = route{}, route{}, OutputStatus{}
		wanted, wantedLayout = defaultRate, stereoLayout
		retryDelay = origRetryDelay
		mu.Unlock()
		for start := time.Now(); activeCloses.Load() != activeOpens.Load(); time.Sleep(time.Millisecond) {
			signalOutput()
			if time.Since(start) > 10*time.Second {
				t.Error("stand-in device never closed during cleanup")
				break
			}
		}
		openOutput = origOpen
		openOutputChannels = origOpenCh
		mu.Lock()
		standIn = origStandIn
		mu.Unlock()
		setErr(nil)
	})

	mu.Lock()
	testMode = false
	reopens++
	mu.Unlock()

	// 96 kHz 6ch would otherwise trigger 3 opens (6ch@96k, 2ch@96k, 2ch@48k).
	p := NewSound(96000, 6, make([]float32, 96000*6)).NewPlayer().SetLoop(true)
	defer p.Close()
	p.Play()

	waitFor(t, "stand-in device", stood)
	if got := openCalls.Load(); got != 1 {
		t.Fatalf("open calls for unavailable backend = %d, want 1 (no stereo/48k retry amplification)", got)
	}
	p.Close()
}

// Regression test: natural idle close (idled == true, without changing reopens
// or switching devices) must reset retryFailures so the next playback attempt
// restarts backoff at failure 1 (2s) instead of continuing from failure 4 (16s).
func TestOutputBackoffResetsOnNaturalIdleClose(t *testing.T) {
	setup(t)

	origOpen := openOutput
	origOpenCh := openOutputChannels
	origStandIn := standIn
	origRetryDelay := retryDelay
	origIdleClose := idleClose

	var (
		activeOpens   atomic.Int32
		activeCloses  atomic.Int32
		failEvents    = make(chan int, 16)
		appliedDelays = make(chan time.Duration, 16)
		closedCh      = make(chan struct{}, 16)
	)

	mu.Lock()
	idleClose = 50 * time.Millisecond
	retryDelay = func(failures int) time.Duration {
		select {
		case failEvents <- failures:
		default:
		}
		// Keep failures 1 and 2 short, and failure 3 long enough that closing
		// the player triggers natural idleClose (50ms) rather than errRetry.
		if failures <= 2 {
			return 15 * time.Millisecond
		}
		return 2 * time.Second
	}
	standIn = func(retry bool, rate int) device {
		activeOpens.Add(1)
		return &signalingTrackedNull{
			trackedNull: trackedNull{
				nullDevice: newNullDevice(retry, rate),
				closes:     &activeCloses,
				appliedCh:  appliedDelays,
			},
			closedCh: closedCh,
		}
	}
	mu.Unlock()

	openOutput = func(time.Duration, int) (device, int, error) {
		return nil, 0, fmtErrBackend(errors.New("simulated daemon down"))
	}
	openOutputChannels = func(ahead time.Duration, rate int, _ speakerLayout) (device, int, error) {
		return openOutput(ahead, rate)
	}

	t.Cleanup(func() {
		mu.Lock()
		testMode = true
		for _, v := range voices {
			v.close()
		}
		voices = nil
		selected, previous, status = route{}, route{}, OutputStatus{}
		retryDelay = origRetryDelay
		idleClose = origIdleClose
		mu.Unlock()
		for start := time.Now(); activeCloses.Load() != activeOpens.Load(); time.Sleep(time.Millisecond) {
			signalOutput()
			if time.Since(start) > 10*time.Second {
				t.Error("stand-in device never closed during cleanup")
				break
			}
		}
		openOutput = origOpen
		openOutputChannels = origOpenCh
		mu.Lock()
		standIn = origStandIn
		mu.Unlock()
		setErr(nil)
	})

	mu.Lock()
	testMode = false
	reopens++
	mu.Unlock()

	p1 := NewSound(defaultRate, 1, make([]float32, defaultRate*5)).NewPlayer().SetLoop(true)
	defer p1.Close()
	p1.Play()

	for want := 1; want <= 3; want++ {
		if got := waitFor(t, "initial failure", failEvents); got != want {
			t.Fatalf("initial failure count = %d, want %d", got, want)
		}
		waitFor(t, "initial applied delay", appliedDelays)
	}

	// Stop playback without touching reopens or calling Select; wait for the
	// stand-in device to close naturally after idleClose.
	p1.Close()
	deadline := time.Now().Add(5 * time.Second)
	for activeCloses.Load() != activeOpens.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("natural idle close never occurred (opens=%d closes=%d)", activeOpens.Load(), activeCloses.Load())
		}
		select {
		case <-closedCh:
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Start a fresh player with no reopen or device change: retryFailures must
	// have been reset to 0 by natural idle close, so the next failure is 1.
	p2 := NewSound(defaultRate, 1, make([]float32, defaultRate*5)).NewPlayer().SetLoop(true)
	defer p2.Close()
	p2.Play()

	if got := waitFor(t, "post-idle failure", failEvents); got != 1 {
		t.Fatalf("failure count after natural idle close = %d, want 1 (2s initial backoff)", got)
	}
	if gotDelay := waitFor(t, "post-idle applied delay", appliedDelays); gotDelay != 15*time.Millisecond {
		t.Fatalf("post-idle applied delay = %v, want 15ms (tier 1)", gotDelay)
	}
	if got := retryBackoff(1); got != 2*time.Second {
		t.Fatalf("retryBackoff(1) = %v, want 2s", got)
	}
	p2.Close()
}

type signalingTrackedNull struct {
	trackedNull
	closedCh chan struct{}
}

func (d *signalingTrackedNull) close() {
	d.trackedNull.close()
	select {
	case d.closedCh <- struct{}{}:
	default:
	}
}

type trackedNull struct {
	*nullDevice
	closes    *atomic.Int32
	appliedCh chan time.Duration
}

func (d *trackedNull) setRetryDelay(delay time.Duration) {
	d.nullDevice.setRetryDelay(delay)
	if d.appliedCh != nil {
		select {
		case d.appliedCh <- delay:
		default:
		}
	}
}

func (d *trackedNull) close() {
	d.nullDevice.close()
	d.closes.Add(1)
}

func fmtErrBackend(err error) error {
	return errors.Join(errBackendUnavailable, err)
}
